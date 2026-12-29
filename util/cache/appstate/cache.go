package appstate

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	appv1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"
	"github.com/argoproj/argo-cd/v3/util/env"
)

var (
	ErrCacheMiss  = cacheutil.ErrCacheMiss
	treeShardSize = env.ParseInt64FromEnv("ARGOCD_APPLICATION_TREE_SHARD_SIZE", 0, 0, 1000)
)

const (
	clusterInfoCacheExpiration = 10 * time.Minute
)

type Cache struct {
	Cache                   *cacheutil.Cache
	appStateCacheExpiration time.Duration
}

func NewCache(cache *cacheutil.Cache, appStateCacheExpiration time.Duration) *Cache {
	return &Cache{cache, appStateCacheExpiration}
}

func AddCacheFlagsToCmd(cmd *cobra.Command, opts ...cacheutil.Options) func() (*Cache, error) {
	var appStateCacheExpiration time.Duration

	cmd.Flags().DurationVar(&appStateCacheExpiration, "app-state-cache-expiration", env.ParseDurationFromEnv("ARGOCD_APP_STATE_CACHE_EXPIRATION", 1*time.Hour, 0, 10*time.Hour), "Cache expiration for app state")

	cacheFactory := cacheutil.AddCacheFlagsToCmd(cmd, opts...)

	return func() (*Cache, error) {
		cache, err := cacheFactory()
		if err != nil {
			return nil, err
		}
		return NewCache(cache, appStateCacheExpiration), nil
	}
}

func (c *Cache) GetItem(key string, item any) error {
	return c.Cache.GetItem(key, item)
}

func (c *Cache) SetItem(key string, item any, expiration time.Duration, deletion bool) error {
	return c.Cache.SetItem(key, item, &cacheutil.CacheActionOpts{Expiration: expiration, Delete: deletion})
}

func appManagedResourcesKey(appName string) string {
	return "app|managed-resources|" + appName
}

func (c *Cache) GetAppManagedResources(appName string, res *[]*appv1.ResourceDiff) error {
	err := c.GetItem(appManagedResourcesKey(appName), &res)
	return err
}

func (c *Cache) SetAppManagedResources(appName string, managedResources []*appv1.ResourceDiff) error {
	sort.Slice(managedResources, func(i, j int) bool {
		return managedResources[i].FullName() < managedResources[j].FullName()
	})
	return c.SetItem(appManagedResourcesKey(appName), managedResources, c.appStateCacheExpiration, managedResources == nil)
}

func appResourcesTreeKey(appName string, shard int64) string {
	key := "app|resources-tree|" + appName
	if shard > 0 {
		key = key + "|" + strconv.FormatInt(shard, 10)
	}
	return key
}

func appReconciledAtKey(appName string) string {
	return "app|reconciled-at|" + appName
}

func (c *Cache) GetAppReconciledAt(appName string, res *time.Time) error {
	return c.GetItem(appReconciledAtKey(appName), res)
}

// SetAppReconciledAt stores when the app was last reconciled; nil deletes it.
func (c *Cache) SetAppReconciledAt(appName string, reconciledAt *time.Time) error {
	return c.SetItem(appReconciledAtKey(appName), reconciledAt, c.appStateCacheExpiration, reconciledAt == nil)
}

// InvalidateAppReconciledAtLocal drops this controller's in-memory copy of the app's reconcile
// time, so the next read reaches the external cache.
func (c *Cache) InvalidateAppReconciledAtLocal(appName string) {
	c.Cache.InvalidateLocalItem(appReconciledAtKey(appName))
}

func clusterInfoKey(server string) string {
	return "cluster|info|" + server
}

func (c *Cache) GetAppResourcesTree(appName string, res *appv1.ApplicationTree) error {
	err := c.GetItem(appResourcesTreeKey(appName, 0), &res)
	if res.ShardsCount > 1 {
		for i := int64(1); i < res.ShardsCount; i++ {
			var shard appv1.ApplicationTree
			err = c.GetItem(appResourcesTreeKey(appName, i), &shard)
			if err != nil {
				return err
			}
			res.Merge(&shard)
		}
	}
	return err
}

func (c *Cache) OnAppResourcesTreeChanged(ctx context.Context, appName string, callback func() error) error {
	return c.Cache.OnUpdated(ctx, appManagedResourcesKey(appName), callback)
}

func (c *Cache) SetAppResourcesTree(appName string, resourcesTree *appv1.ApplicationTree) error {
	if resourcesTree == nil {
		if err := c.SetItem(appResourcesTreeKey(appName, 0), resourcesTree, c.appStateCacheExpiration, true); err != nil {
			return err
		}
	} else {
		// Splitting resource tree into shards reduces number of Redis SET calls and therefore amount of traffic sent
		// from controller to Redis. Controller still stores each shard in cache but util/cache/twolevelclient.go
		// forwards request to Redis only if shard actually changes.
		for i, shard := range resourcesTree.GetShards(treeShardSize) {
			if err := c.SetItem(appResourcesTreeKey(appName, int64(i)), shard, c.appStateCacheExpiration, false); err != nil {
				return err
			}
		}
	}

	return c.Cache.NotifyUpdated(appManagedResourcesKey(appName))
}

// InvalidateAppLocalState drops this controller's in-memory copies of the app's managed resources
// and resource tree, so the next write always reaches the external cache. Call it when another
// controller may have written these keys since this one last did, e.g. when the app's destination
// moves to a cluster managed by this controller.
func (c *Cache) InvalidateAppLocalState(appName string) {
	c.Cache.InvalidateLocalItem(appManagedResourcesKey(appName))
	var tree appv1.ApplicationTree
	if err := c.Cache.GetLocalItem(appResourcesTreeKey(appName, 0), &tree); err == nil {
		for i := int64(1); i < tree.ShardsCount; i++ {
			c.Cache.InvalidateLocalItem(appResourcesTreeKey(appName, i))
		}
	}
	c.Cache.InvalidateLocalItem(appResourcesTreeKey(appName, 0))
}

func (c *Cache) SetClusterInfo(server string, info *appv1.ClusterInfo) error {
	return c.SetItem(clusterInfoKey(server), info, clusterInfoCacheExpiration, info == nil)
}

func (c *Cache) GetClusterInfo(server string, res *appv1.ClusterInfo) error {
	err := c.GetItem(clusterInfoKey(server), &res)
	return err
}
