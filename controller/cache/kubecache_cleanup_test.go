package cache

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/cache/mocks"
	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/controller/metrics"
	"github.com/argoproj/argo-cd/v3/controller/sharding"
	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	dbmocks "github.com/argoproj/argo-cd/v3/util/db/mocks"
)

func seedClusterKubeCache(t *testing.T, server string) (string, string) {
	t.Helper()
	clusterDir := kube.ClusterKubeCacheDir(server)
	require.NotEmpty(t, clusterDir)
	require.NoError(t, os.MkdirAll(filepath.Join(clusterDir, "http"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(clusterDir, "http", "openapi-entry"), []byte("cached"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(clusterDir, "discovery"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(clusterDir, "discovery", "servergroups.json"), []byte("{}"), 0o600))

	legacyDir := kube.LegacyDiscoveryCacheDir(server)
	require.NotEmpty(t, legacyDir)
	require.NoError(t, os.MkdirAll(legacyDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(legacyDir, "servergroups.json"), []byte("{}"), 0o600))

	return clusterDir, legacyDir
}

func TestHandleDeleteEvent_CleansUpKubeCacheDir(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	removedServer := "https://10.0.0.1:6443"
	activeServer := "https://10.0.0.2:6443"

	removedClusterDir, removedLegacyDir := seedClusterKubeCache(t, removedServer)
	activeClusterDir, activeLegacyDir := seedClusterKubeCache(t, activeServer)

	removedCache := &mocks.ClusterCache{}
	removedCache.EXPECT().Invalidate().Return().Once()
	activeCache := &mocks.ClusterCache{}

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			removedServer: removedCache,
			activeServer:  activeCache,
		},
		hosts: map[string]*clusterHostsEntry{
			removedServer: {},
			activeServer:  {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	c.handleDeleteEvent(removedServer)

	removedCache.AssertExpectations(t)
	assert.NoDirExists(t, removedClusterDir)
	assert.NoDirExists(t, removedLegacyDir)
	assert.DirExists(t, activeClusterDir)
	assert.DirExists(t, activeLegacyDir)
	assert.FileExists(t, filepath.Join(activeClusterDir, "http", "openapi-entry"))
	assert.FileExists(t, filepath.Join(activeLegacyDir, "servergroups.json"))
}

func TestHandleModEvent_ShardMigrationCleansUpKubeCacheDir(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	migratedServer := "https://[2001:db8::1]:6443"
	retainedServer := "https://retained-cluster.example.com:6443"

	migratedClusterDir, migratedLegacyDir := seedClusterKubeCache(t, migratedServer)
	retainedClusterDir, retainedLegacyDir := seedClusterKubeCache(t, retainedServer)

	migratedCache := &mocks.ClusterCache{}
	migratedCache.EXPECT().Invalidate().Return().Once()
	retainedCache := &mocks.ClusterCache{}

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(2).Maybe()

	shard0 := int64(0)
	shard1 := int64(1)
	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			migratedServer: migratedCache,
			retainedServer: retainedCache,
		},
		hosts: map[string]*clusterHostsEntry{
			migratedServer: {},
			retainedServer: {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 2, common.DefaultShardingAlgorithm),
	}

	// Move migratedServer from shard 0 to shard 1 so this controller (shard 0) no longer handles it.
	c.handleModEvent(
		&appv1.Cluster{Server: migratedServer, Shard: &shard0},
		&appv1.Cluster{Server: migratedServer, Shard: &shard1},
	)

	migratedCache.AssertExpectations(t)
	assert.NotContains(t, c.clusters, migratedServer)
	assert.NoDirExists(t, migratedClusterDir)
	assert.NoDirExists(t, migratedLegacyDir)
	assert.DirExists(t, retainedClusterDir)
	assert.DirExists(t, retainedLegacyDir)
}

func TestHandleModEvent_ShardMigrationCleansUpWhenCacheEntryAbsent(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	migratedServer := "https://dropped-before-migration.example.com:6443"
	retainedServer := "https://retained-after-migration.example.com:6443"

	migratedClusterDir, migratedLegacyDir := seedClusterKubeCache(t, migratedServer)
	retainedClusterDir, retainedLegacyDir := seedClusterKubeCache(t, retainedServer)

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(2).Maybe()

	shard0 := int64(0)
	shard1 := int64(1)
	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			retainedServer: &mocks.ClusterCache{},
		},
		hosts: map[string]*clusterHostsEntry{
			retainedServer: {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 2, common.DefaultShardingAlgorithm),
	}

	// Simulate a cluster whose in-memory entry was dropped earlier (e.g. by dropClusterCache)
	// before being reassigned to another shard.
	c.handleModEvent(
		&appv1.Cluster{Server: migratedServer, Shard: &shard0},
		&appv1.Cluster{Server: migratedServer, Shard: &shard1},
	)

	assert.NoDirExists(t, migratedClusterDir)
	assert.NoDirExists(t, migratedLegacyDir)
	assert.DirExists(t, retainedClusterDir)
	assert.DirExists(t, retainedLegacyDir)
}

func TestHandleModEvent_SameShardKeepsKubeCacheDir(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	server := "https://10.0.0.5:6443"
	clusterDir, legacyDir := seedClusterKubeCache(t, server)

	clusterCache := &mocks.ClusterCache{}
	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			server: clusterCache,
		},
		hosts: map[string]*clusterHostsEntry{
			server: {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	c.handleModEvent(
		&appv1.Cluster{Server: server, Config: appv1.ClusterConfig{Username: "same"}},
		&appv1.Cluster{Server: server, Config: appv1.ClusterConfig{Username: "same"}},
	)

	assert.Contains(t, c.clusters, server)
	assert.DirExists(t, clusterDir)
	assert.DirExists(t, legacyDir)
}

func TestCleanupClusterKubeCache_PreservesSharedSanitizedHost(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	// Both servers sanitize to 10.0.0.1_6443 in both per-cluster and legacy discovery directories.
	serverHTTPS := "https://10.0.0.1:6443"
	serverHTTP := "http://10.0.0.1:6443"

	clusterDir, legacyDir := seedClusterKubeCache(t, serverHTTPS)
	require.Equal(t, clusterDir, kube.ClusterKubeCacheDir(serverHTTP))
	require.Equal(t, legacyDir, kube.LegacyDiscoveryCacheDir(serverHTTP))

	cacheHTTPS := &mocks.ClusterCache{}
	cacheHTTPS.EXPECT().Invalidate().Return().Once()
	cacheHTTP := &mocks.ClusterCache{}
	cacheHTTP.EXPECT().Invalidate().Return().Once()

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			serverHTTPS: cacheHTTPS,
			serverHTTP:  cacheHTTP,
		},
		hosts: map[string]*clusterHostsEntry{
			serverHTTPS: {},
			serverHTTP:  {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	// Deleting one server must keep the shared cache intact while the other remains active.
	c.handleDeleteEvent(serverHTTPS)
	assert.DirExists(t, clusterDir)
	assert.DirExists(t, legacyDir)

	// Deleting the remaining server removes the shared cache directories.
	c.handleDeleteEvent(serverHTTP)
	assert.NoDirExists(t, clusterDir)
	assert.NoDirExists(t, legacyDir)
}

func TestCleanupClusterKubeCache_PreservesDescendantLegacyDiscoveryDir(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	parentServer := "https://rancher.example.com/k8s/clusters"
	childServer := "https://rancher.example.com/k8s/clusters/c-1"

	parentClusterDir, parentLegacyDir := seedClusterKubeCache(t, parentServer)
	childClusterDir, childLegacyDir := seedClusterKubeCache(t, childServer)

	parentCache := &mocks.ClusterCache{}
	parentCache.EXPECT().Invalidate().Return().Once()
	childCache := &mocks.ClusterCache{}
	childCache.EXPECT().Invalidate().Return().Once()

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			parentServer: parentCache,
			childServer:  childCache,
		},
		hosts: map[string]*clusterHostsEntry{
			parentServer: {},
			childServer:  {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	c.handleDeleteEvent(parentServer)

	// Per-cluster directories are flat siblings, so parentServer's isolated cache is safely removed.
	assert.NoDirExists(t, parentClusterDir)
	assert.DirExists(t, childClusterDir)

	// In legacy discovery/, parentLegacyDir is an ancestor of childLegacyDir, so it must be preserved
	// while childServer is still active.
	assert.DirExists(t, parentLegacyDir)
	assert.DirExists(t, childLegacyDir)

	// Once childServer is also deleted, the previously deferred parent legacy directory is reclaimed too.
	c.handleDeleteEvent(childServer)
	assert.NoDirExists(t, childClusterDir)
	assert.NoDirExists(t, childLegacyDir)
	assert.NoDirExists(t, parentLegacyDir)
}

func TestCleanupClusterKubeCache_ContinuesAfterRemoveError(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	server := "https://10.0.0.99:6443"
	clusterDir, legacyDir := seedClusterKubeCache(t, server)

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{},
		removeKubeCacheDir: func(path string) error {
			if path == clusterDir {
				return errors.New("simulated removal failure")
			}
			return os.RemoveAll(path)
		},
	}

	c.cleanupClusterKubeCache(server)

	// Removal failure on one directory is logged and must not block cleaning up remaining directories.
	assert.DirExists(t, clusterDir)
	assert.NoDirExists(t, legacyDir)
}

func TestCleanupClusterKubeCache_InClusterResolvesServiceHostPort(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")

	svcClusterDir, svcLegacyDir := seedClusterKubeCache(t, appv1.KubernetesInternalAPIServerAddr)
	ipClusterDir, ipLegacyDir := seedClusterKubeCache(t, "https://10.96.0.1:443")

	inClusterCache := &mocks.ClusterCache{}
	inClusterCache.EXPECT().Invalidate().Return().Once()

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(2).Maybe()

	shard0 := int64(0)
	shard1 := int64(1)
	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			appv1.KubernetesInternalAPIServerAddr: inClusterCache,
		},
		hosts: map[string]*clusterHostsEntry{
			appv1.KubernetesInternalAPIServerAddr: {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 2, common.DefaultShardingAlgorithm),
	}

	c.handleModEvent(
		&appv1.Cluster{Server: appv1.KubernetesInternalAPIServerAddr, Shard: &shard0},
		&appv1.Cluster{Server: appv1.KubernetesInternalAPIServerAddr, Shard: &shard1},
	)

	assert.NoDirExists(t, svcClusterDir)
	assert.NoDirExists(t, svcLegacyDir)
	assert.NoDirExists(t, ipClusterDir)
	assert.NoDirExists(t, ipLegacyDir)
}

func TestCleanupClusterKubeCache_UnsetEnvIsNoOp(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, "")
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	homeCacheDir := filepath.Join(fakeHome, ".kube", "cache", "discovery", "10.0.0.1_6443")
	require.NoError(t, os.MkdirAll(homeCacheDir, 0o750))
	sentinel := filepath.Join(homeCacheDir, "servergroups.json")
	require.NoError(t, os.WriteFile(sentinel, []byte("{}"), 0o600))

	removedCache := &mocks.ClusterCache{}
	removedCache.EXPECT().Invalidate().Return().Once()

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			"https://10.0.0.1:6443": removedCache,
		},
		hosts: map[string]*clusterHostsEntry{
			"https://10.0.0.1:6443": {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	c.handleDeleteEvent("https://10.0.0.1:6443")

	assert.FileExists(t, sentinel, "~/.kube/cache must never be touched when KUBECACHEDIR is unset")
}

func TestCleanupClusterKubeCache_RejectsPathTraversal(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	escapeDir := filepath.Join(cacheRoot, "escape")
	discoveryRoot := filepath.Join(cacheRoot, "discovery")
	clustersRoot := filepath.Join(cacheRoot, "clusters")
	for _, dir := range []string{escapeDir, discoveryRoot, clustersRoot} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "keep"), []byte("keep"), 0o600))
	}

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	maliciousServers := []string{
		"",
		"https://",
		"https://.",
		"https://..",
		"https://../escape",
		`https://..\escape`,
		"https://cluster/../../escape",
	}

	c := &liveStateCache{
		clusters:        map[string]cache.ClusterCache{},
		hosts:           map[string]*clusterHostsEntry{},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	for _, srv := range maliciousServers {
		c.handleDeleteEvent(srv)
	}

	for _, dir := range []string{escapeDir, discoveryRoot, clustersRoot} {
		assert.FileExists(t, filepath.Join(dir, "keep"), "directory %s must remain intact", dir)
	}
}

func TestHandleDeleteEvent_ConcurrentCleanupNoRace(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	const numDeleted = 16
	survivingServer := "https://surviving-cluster.example.com:6443"
	survivingClusterDir, survivingLegacyDir := seedClusterKubeCache(t, survivingServer)

	db := &dbmocks.ArgoDB{}
	db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

	c := &liveStateCache{
		clusters: map[string]cache.ClusterCache{
			survivingServer: &mocks.ClusterCache{},
		},
		hosts: map[string]*clusterHostsEntry{
			survivingServer: {},
		},
		clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
	}

	servers := make([]string, numDeleted)
	clusterDirs := make([]string, numDeleted)
	legacyDirs := make([]string, numDeleted)
	for i := range numDeleted {
		srv := fmt.Sprintf("https://ephemeral-%d.example.com:6443", i)
		servers[i] = srv
		clusterDirs[i], legacyDirs[i] = seedClusterKubeCache(t, srv)
		m := &mocks.ClusterCache{}
		m.EXPECT().Invalidate().Return().Once()
		c.clusters[srv] = m
		c.hosts[srv] = &clusterHostsEntry{}
	}

	var wg sync.WaitGroup
	for _, srv := range servers {
		wg.Go(func() {
			c.handleDeleteEvent(srv)
		})
	}
	wg.Wait()

	for i := range numDeleted {
		assert.NoDirExists(t, clusterDirs[i])
		assert.NoDirExists(t, legacyDirs[i])
	}
	assert.DirExists(t, survivingClusterDir)
	assert.DirExists(t, survivingLegacyDir)
}

func TestCleanupClusterKubeCache_ConcurrentGetClusterAliasPreservesActiveCache(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(kube.EnvKubeCacheDir, cacheRoot)

	_, settingsMgr := fixtures(t.Context(), nil)
	serverHTTPS := "https://10.0.0.42:6443"
	serverHTTP := "http://10.0.0.42:6443"

	for i := range 10 {
		clusterDir, _ := seedClusterKubeCache(t, serverHTTPS)
		require.Equal(t, clusterDir, kube.ClusterKubeCacheDir(serverHTTP))

		db := &dbmocks.ArgoDB{}
		db.EXPECT().GetApplicationControllerReplicas().Return(1).Maybe()

		c := &liveStateCache{
			clusters:        map[string]cache.ClusterCache{},
			hosts:           map[string]*clusterHostsEntry{},
			clusterSharding: sharding.NewClusterSharding(db, 0, 1, common.DefaultShardingAlgorithm),
			settingsMgr:     settingsMgr,
			metricsServer:   &metrics.MetricsServer{},
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.cleanupClusterKubeCache(serverHTTPS)
		}()
		go func() {
			defer wg.Done()
			_, err := c.getCluster(&appv1.Cluster{Server: serverHTTP})
			assert.NoError(t, err)
			activeMarker := filepath.Join(clusterDir, "http", fmt.Sprintf("active-%d", i))
			assert.NoError(t, os.MkdirAll(filepath.Dir(activeMarker), 0o750))
			assert.NoError(t, os.WriteFile(activeMarker, []byte("ok"), 0o600))
		}()
		wg.Wait()

		activeMarker := filepath.Join(clusterDir, "http", fmt.Sprintf("active-%d", i))
		assert.FileExists(t, activeMarker, "cleanup must not delete cache directory after getCluster activates an alias")
	}
}
