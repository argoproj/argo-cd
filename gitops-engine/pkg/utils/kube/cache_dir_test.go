package kube

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
)

func TestClusterKubeCacheDir(t *testing.T) {
	t.Run("unset KUBECACHEDIR returns empty", func(t *testing.T) {
		t.Setenv(EnvKubeCacheDir, "")
		assert.Empty(t, ClusterKubeCacheDir("https://10.0.0.1:6443"))
		assert.Empty(t, LegacyDiscoveryCacheDir("https://10.0.0.1:6443"))
	})

	t.Run("whitespace KUBECACHEDIR returns empty", func(t *testing.T) {
		t.Setenv(EnvKubeCacheDir, "   ")
		assert.Empty(t, ClusterKubeCacheDir("https://10.0.0.1:6443"))
		assert.Empty(t, LegacyDiscoveryCacheDir("https://10.0.0.1:6443"))
	})

	t.Run("sanitization and boundaries", func(t *testing.T) {
		cacheRoot := t.TempDir()
		t.Setenv(EnvKubeCacheDir, cacheRoot)

		cases := []struct {
			name            string
			host            string
			wantClusterDir  string
			wantLegacyDisco string
		}{
			{
				name:            "https with port",
				host:            "https://10.0.0.1:6443",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "10.0.0.1_6443"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "10.0.0.1_6443"),
			},
			{
				name:            "https with trailing slash",
				host:            "https://10.0.0.1:6443/",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "10.0.0.1_6443"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "10.0.0.1_6443"),
			},
			{
				name:            "http scheme",
				host:            "http://10.0.0.1:6443",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "10.0.0.1_6443"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "10.0.0.1_6443"),
			},
			{
				name:            "hyphenated DNS host matches cli-runtime underscore replacement",
				host:            "https://my-cluster.us-east-1.eks.amazonaws.com",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "my_cluster.us_east_1.eks.amazonaws.com"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "my_cluster.us_east_1.eks.amazonaws.com"),
			},
			{
				name:            "IPv6 with port",
				host:            "https://[2001:db8::1]:6443",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "_2001_db8__1__6443"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "_2001_db8__1__6443"),
			},
			{
				name:            "in-cluster default service host",
				host:            "https://kubernetes.default.svc",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "kubernetes.default.svc"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "kubernetes.default.svc"),
			},
			{
				name:            "path-prefixed server",
				host:            "https://rancher.example.com:6443/k8s/clusters/c-abc",
				wantClusterDir:  filepath.Join(cacheRoot, "clusters", "rancher.example.com_6443_k8s_clusters_c_abc"),
				wantLegacyDisco: filepath.Join(cacheRoot, "discovery", "rancher.example.com_6443", "k8s", "clusters", "c_abc"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.wantClusterDir, ClusterKubeCacheDir(tc.host))
				assert.Equal(t, tc.wantLegacyDisco, LegacyDiscoveryCacheDir(tc.host))
			})
		}
	})

	t.Run("bounds long proxy URLs within 255 bytes with distinct digests", func(t *testing.T) {
		cacheRoot := t.TempDir()
		t.Setenv(EnvKubeCacheDir, cacheRoot)

		sharedPrefix := "https://proxy.example.com:6443/" + strings.Repeat("tenant/", 35)
		hostA := sharedPrefix + "clusters/cluster-alpha"
		hostB := sharedPrefix + "clusters/cluster-beta"
		hostC := sharedPrefix + "clusters/cluster_alpha"

		dirA := ClusterKubeCacheDir(hostA)
		dirB := ClusterKubeCacheDir(hostB)
		dirC := ClusterKubeCacheDir(hostC)

		for _, dir := range []string{dirA, dirB, dirC} {
			require.NotEmpty(t, dir)
			assert.Equal(t, filepath.Join(cacheRoot, "clusters"), filepath.Dir(dir))
			base := filepath.Base(dir)
			assert.LessOrEqual(t, len(base), maxClusterCacheDirNameLen)
			assert.True(t, strings.HasPrefix(base, "proxy.example.com_6443_tenant_"))
		}
		assert.NotEqual(t, dirA, dirB)
		assert.NotEqual(t, dirA, dirC)
		assert.Equal(t, dirA, ClusterKubeCacheDir(hostA+"/"))
	})

	t.Run("rejects empty and path-traversal hosts", func(t *testing.T) {
		cacheRoot := t.TempDir()
		t.Setenv(EnvKubeCacheDir, cacheRoot)

		invalidHosts := []string{
			"",
			"   ",
			"https://",
			"http://",
			"https:///",
			".",
			"..",
			"https://.",
			"https://..",
			"https://../escape",
			`https://..\escape`,
			"https://host/../../escape",
			"../../escape",
			"https://host/./sub",
		}

		for _, host := range invalidHosts {
			assert.Empty(t, ClusterKubeCacheDir(host), "ClusterKubeCacheDir should reject %q", host)
			assert.Empty(t, LegacyDiscoveryCacheDir(host), "LegacyDiscoveryCacheDir should reject %q", host)
		}
	})
}

func TestKubeCacheDirCovers(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	parent := filepath.Join(root, "discovery", "rancher.example.com", "k8s", "clusters")
	child := filepath.Join(parent, "c_1")
	siblingPrefix := filepath.Join(root, "discovery", "rancher.example.com", "k8s", "clusters-other")

	assert.True(t, KubeCacheDirCovers(parent, parent))
	assert.True(t, KubeCacheDirCovers(parent, child))
	assert.False(t, KubeCacheDirCovers(child, parent))
	assert.False(t, KubeCacheDirCovers(parent, siblingPrefix))
	assert.False(t, KubeCacheDirCovers("", child))
	assert.False(t, KubeCacheDirCovers(parent, ""))
}

func TestJoinStrictSubpath(t *testing.T) {
	t.Parallel()

	base := filepath.Join(t.TempDir(), "clusters")
	assert.Equal(t, filepath.Join(base, "cluster_a"), joinStrictSubpath(base, "cluster_a"))
	assert.Empty(t, joinStrictSubpath(base, ""))
	assert.Empty(t, joinStrictSubpath(base, "."))
	assert.Empty(t, joinStrictSubpath(base, ".."))
	assert.Empty(t, joinStrictSubpath(base, filepath.Join("..", "escape")))

	assert.False(t, isStrictlySubpath(base, base))
	assert.False(t, isStrictlySubpath(base, "relative/path"))
}

func TestKubeCmdFactory_IsolatesClusterCacheDir(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(EnvKubeCacheDir, cacheRoot)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("ETag", `"test-etag"`)
		switch r.URL.Path {
		case "/api":
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
		case "/apis":
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
		case "/openapi/v3":
			_, _ = w.Write([]byte(`{"paths":{"api/v1":{"serverRelativeURL":"/openapi/v3/api/v1?hash=abc"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := &rest.Config{Host: srv.URL}
	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, WriteKubeConfig(cfg, "", kubeconfigPath))

	fact := kubeCmdFactory(kubeconfigPath, "", cfg)
	disco, err := fact.ToDiscoveryClient()
	require.NoError(t, err)

	_, err = disco.ServerGroups()
	require.NoError(t, err)
	_, err = disco.OpenAPIV3().Paths()
	require.NoError(t, err)

	clusterDir := ClusterKubeCacheDir(srv.URL)
	require.NotEmpty(t, clusterDir)

	// Both HTTP (OpenAPI) and discovery caches must live inside the per-cluster cache directory.
	httpEntries, err := os.ReadDir(filepath.Join(clusterDir, "http"))
	require.NoError(t, err)
	assert.NotEmpty(t, httpEntries, "expected per-cluster http cache files to be created")
	assert.DirExists(t, filepath.Join(clusterDir, "discovery"))

	// Shared top-level http/ and discovery/ directories must not be created.
	assert.NoDirExists(t, filepath.Join(cacheRoot, "http"))
	assert.NoDirExists(t, filepath.Join(cacheRoot, "discovery"))
}

func TestKubeCmdFactory_LongProxyURLCachesOnDisk(t *testing.T) {
	cacheRoot := t.TempDir()
	t.Setenv(EnvKubeCacheDir, cacheRoot)

	longPath := "/" + strings.Repeat("segment/", 35) + "clusters/c-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=3600")
		w.Header().Set("ETag", `"long-proxy-etag"`)
		switch r.URL.Path {
		case longPath + "/api":
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
		case longPath + "/apis":
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
		case longPath + "/openapi/v3":
			_, _ = w.Write([]byte(`{"paths":{"api/v1":{"serverRelativeURL":"` + longPath + `/openapi/v3/api/v1?hash=abc"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	longHost := srv.URL + longPath
	cfg := &rest.Config{Host: longHost}
	kubeconfigPath := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, WriteKubeConfig(cfg, "", kubeconfigPath))

	fact := kubeCmdFactory(kubeconfigPath, "", cfg)
	disco, err := fact.ToDiscoveryClient()
	require.NoError(t, err)

	_, err = disco.ServerGroups()
	require.NoError(t, err)
	_, err = disco.OpenAPIV3().Paths()
	require.NoError(t, err)

	clusterDir := ClusterKubeCacheDir(longHost)
	require.NotEmpty(t, clusterDir)
	assert.LessOrEqual(t, len(filepath.Base(clusterDir)), maxClusterCacheDirNameLen)

	httpEntries, err := os.ReadDir(filepath.Join(clusterDir, "http"))
	require.NoError(t, err)
	assert.NotEmpty(t, httpEntries, "expected per-cluster http cache files for long proxy URL")
	assert.DirExists(t, filepath.Join(clusterDir, "discovery"))
}
